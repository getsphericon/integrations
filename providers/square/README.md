# Square

The account is the access token of the seller's own application (`accessToken`) and its `environment`,
`production` (the default) or `sandbox`. `CheckConnection` returns the merchant id as `account_id`, with
`sandbox-` before it for a Sandbox seller, and every read and subscription refuses a token of another
merchant. A personal access token is not scoped; the adapter reads merchants, locations, customers,
orders, payments and refunds and writes only its webhook subscription. The adapter takes
`catalog.Options.HTTPClient`, sends the token to `connect.squareup.com` or `connect.squareupsandbox.com`
only, follows no redirect and reads at most 8 MiB of an answer.

The `customers` stream reads the customer directory, and on a period the profiles changed in it. A
customer who unsubscribed from the seller's marketing emails is `UNSUBSCRIBED`; Square records no
opt-in of the person's own, so nobody is `SUBSCRIBED`.

The `orders` stream reads the orders of every location, ten locations at a time and ten orders to a
page, as each takes reads of its payments and refunds; returned orders and buyers are read in batches. An order counts once a payment of it is
`COMPLETED`, by card, cash or a payment the seller took elsewhere and recorded; a draft, an approved,
failed or voided payment does not count, and a partly paid order counts. The buyer is the email address
of the order's customer profile, else of the payment's, else the one given with the payment, else that
of a pickup by one of those customers; another who collects and the recipient of a shipment or a
delivery are not taken for the buyer. An order with none, such as an anonymous sale at the counter or
one of a person known by phone alone, is left out. Square adds the customer to a payment on its own
time, so `ResolveNotification` answers `TEMPORARILY_UNAVAILABLE` for an order that names nobody while
its payment is under five minutes old and has no customer.

The order's time is that of the first completed payment, its total is Square's `total_money`, tips
included, and its refunds are the completed ones of its payments, each with its own time. An exchange
is an order that returns goods and sells others: its total is `net_amounts.total_money` and it has no
lines, and one that nets nothing or less is left out. A refund makes a return order of its own, so a
period of changes also reports the order each return in it was made of. A cancelled order that was paid
carries `cancelled_at`. Line items carry no product id, and the name of a custom amount, typed at the
sale, is left out. A page cursor lives five minutes; a page asked for later is read again
from the start of its locations.

The `orders` topic keeps a webhook subscription of the application for `order.created`, `order.updated`,
`payment.created`, `payment.updated`, `refund.created` and `refund.updated`; a sale at the point of sale
is announced by its payment. The subscription's signature key comes back as `verification_settings`; for
one made by hand put it into the `signatureKey` reception setting. The signature is over the
subscription's address and the body, so the caller passes `url` to `VerifyCallback` exactly as it was
subscribed. It carries no time: a repeat is known by its event id. A callback names a payment or an
order, and `ResolveNotification` reads it.

Logo: [source](https://github.com/square.png?size=128)
