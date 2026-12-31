# Shopify

The OAuth application requests `read_customers` and `read_orders` together. Keep authorization
state, the store identity, encrypted tokens and import checkpoints in the caller. A 400 from the token
endpoint is a refused code or refresh token.

The `orders` stream and the webhooks report each order that was paid, with a financial status of
`paid`, `partially_refunded` or `refunded`, as it stands now. A `partially_paid` order, a deposit or one
an edit added to, is reported once money of it was returned or it was cancelled. The total is the money
received before refunds (`totalReceivedSet`): the order's total price would keep what an edit added and
removed again, and count what a deposit leaves to be paid. A line's quantity is the units that stand:
those an edit removed are gone, and a refund takes none away. A refund's amount is the sum of its
successful refund transactions in the shop currency. A refund with a pending transaction is not
reported yet, and one that returned no money is none. Amounts are written without trailing zeros.

The `orders` topic keeps `orders/paid` and `orders/updated` webhook subscriptions; setting it again adds
what an earlier subscription lacks. A webhook states no order, as its body says neither what was
received nor which units an edit removed. It returns a Notification reference holding the order's id,
and `ResolveNotification` reads the order as the import does. Shopify answers for the orders of the
last 60 days unless the app has `read_all_orders`, so a later change of an older one is ignored as not
found. The import names a paid order the contract cannot hold, and a customer without a readable id, as
`skipped`; a line the contract cannot hold is left out.

A customer's address is `email_proven` when its `marketingState` is `SUBSCRIBED` and its `marketingOptInLevel` is
[`CONFIRMED_OPT_IN`](https://shopify.dev/docs/api/admin-graphql/2026-10/enums/CustomerMarketingOptInLevel): the customer
had to confirm before any marketing. With Shopify's own double opt-in that is
[a click on a link in an email](https://help.shopify.com/en/manual/promoting-marketing/create-marketing/shopify-messaging/email/subscriber-list-management).
Shopify does not tell who wrote the level. An app with `write_customers`
[can set it](https://shopify.dev/docs/api/admin-graphql/2026-10/mutations/customerEmailMarketingConsentUpdate), as when it
moves a list whose people confirmed elsewhere, so the proof is worth what the store's own apps are worth. Staff can also
[merge two profiles](https://help.shopify.com/en/manual/customers/manage-customers), one subscribed and one not, and
choose which address is kept, and staff or the customer can change a profile's address. Shopify does not document what
becomes of the level then.

A `PENDING` customer has not confirmed yet. `SINGLE_OPT_IN` and `UNKNOWN` prove nothing, and `verifiedEmail` is not read: it is
[`true` by default](https://shopify.dev/docs/api/admin-graphql/2026-10/objects/Customer) for a customer made in the admin or
by the API.

Historical reads and live callbacks describe the same purchase: compare them by store and order ID
before applying effects. See
[Shopify setup and order coverage](https://getsphericon.com/docs/integrations/shopify).

Logo: [source](https://shopify-assets.shopifycdn.com/b/shopify-brochure2-assets/8734d76c98437c8ae8a628bbeed3750a.png?format=png)
