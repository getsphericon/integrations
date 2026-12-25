# Chargebee

The account is the `site` name, the part of the address before `.chargebee.com`, and a read-only API key
(`apiKey`) that may read transactional data and the product catalog. The site needs Product Catalog 2.0.
`CheckConnection` returns the site name as `account_id`, so a test site is an account of its own, and renaming
the site changes the account. A site with Product Catalog 1.0 is `SETUP_REQUIRED`. The
`customers` stream reads every customer, or those changed in a period. Chargebee records no marketing
consent.

The customer's own webhook (API version v2) sends events, authenticated with basic authentication of the
customer's choice (`username` and `password` of the reception settings). Chargebee signs nothing and states
no time of sending, so a replayed event passes; it keeps its id. The events reported are Subscription
Started, Subscription Changed, Subscription Cancellation Scheduled, Subscription Canceled, Trial End
Approached (six days ahead), Invoice Paid and Payment Failed. An event names its site only by an internal ID,
so it is not checked against the account: a test site's webhook with the live source's address and password
would be recorded as live, and each source needs a password of its own. An invoice covered wholly by credits
is not reported. A renewal is reported by its payment alone.
A reactivated subscription is Subscription Started. A payment that leaves its invoice open is not Invoice
Paid. The statuses are `trialing`, `active`, `paused` and `canceled`, one that will not renew being
`active` with `cancelsAt`. The callback returns a Notification reference with what the event said in
`facts`, and the person's email beside them; `ResolveNotification` reads the plan of the item price.

Logo: [source](https://avatars.githubusercontent.com/u/539100?s=128&v=4)
