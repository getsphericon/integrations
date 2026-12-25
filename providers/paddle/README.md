# Paddle

Paddle Billing, not Paddle Classic. The account is an API key (`apiKey`) that may read Account, Customers,
Subscriptions and Subscription history, and read and write Notification settings; a key in the old format,
without `pdl_`, is not taken. `CheckConnection` returns the seller's ID as `account_id`, with `:sandbox`
after it for a sandbox key. The `customers` stream reads every active customer. Paddle does not filter them
by change, so the stream reads no changes. A customer who ticked the marketing box of Paddle Checkout is
`SUBSCRIBED`; any other has no answer. A key without `subscription_history.read` or without
`notification_setting.write`, which `CheckConnection` learns from the key's own permissions, imports but cannot
turn the topic on. A key Paddle does not take is `INVALID_CREDENTIALS`, though Paddle answers it with 403.

The `billing` topic keeps one notification destination at the address and returns its secret key, which
verifies the `Paddle-Signature` header. The events reported are Subscription Started, Subscription Changed,
Subscription Cancellation Scheduled, Subscription Canceled, Invoice Paid and Payment Failed. Paddle sends no
notice that a trial is about to end. A transaction of nothing and one without a customer are not reported.
A transaction paid wholly by credit is Invoice Paid. Pauses and resumptions are not reported. A destination
that also receives simulated events is replaced. An update says nothing of what was before and comes with
every renewal, so `ResolveNotification` reads the subscription's history around it, takes the newest entry of
an item or a cancellation no later than the update, and ignores an update that has none. While an update of the
last five minutes has no entry dated near it, it is read again (`TEMPORARILY_UNAVAILABLE`).

Logo: [source](https://avatars.githubusercontent.com/u/6573820?s=128&v=4)
