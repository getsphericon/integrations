# BigCommerce

The account is a store's hash (`storeHash`) and the access token of a store-level API account
(`accessToken`) with the Customers and Orders scopes read-only; webhooks need no scope of their own.
`CheckConnection` returns the store hash as `account_id`. The adapter takes
`catalog.Options.HTTPClient` and sends the token to `api.bigcommerce.com` only. The API answers 404 to a
store hash it does not know, which is read as refused credentials.

The `customers` stream reads the registered customers and then the newsletter's subscribers who signed
up on the storefront, which alone are reported `SUBSCRIBED`, under the id `subscriber-<id>`. The list
keeps no refusal, so nobody is reported unsubscribed, and a sign-up at checkout or one the store added
is no answer, as the store can tick the checkout's box for the shopper.

The `orders` stream and the webhooks report each order money was received for, as it stands now: a
payment status of captured, paid or (partly) refunded. A payment taken outside BigCommerce leaves no
payment status, and such an order counts once it is `Completed`, (partly) `Refunded` or money of it was
returned. One cancelled cannot be told from one never paid, so a paid one that is cancelled with nothing
returned is left out, and its cancellation is not reported. An order set to `Refunded` with no refund
recorded is reported without one. An archived, incomplete or declined order is left out. An order's time is that of its creation, as
BigCommerce keeps none of payment. The total is the one before store credit and gift certificates, in
the currency the shopper paid in. Refunds carry their own times and leave out declined payments; a cancellation gives the order's time
of change. Each order takes a request for its lines, so a page holds ten.

The `orders` topic creates the `store/order/created`, `store/order/updated` and
`store/order/refund/created` webhooks, which send the `webhookSecret` of the reception settings back in
the `X-Webhook-Secret` header. A callback names the order only, and `ResolveNotification` reads it. A
delivery's id is a digest of the body. BigCommerce turns a webhook off after two days of failed
deliveries or 90 days without events; setting the subscription again turns it on. A store lists only
the webhooks of the API account that asks, so turn the topic off before replacing the account, or delete
the old one.

Logo: [source](https://avatars.githubusercontent.com/u/186342?s=128&v=4)
