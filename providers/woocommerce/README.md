# WooCommerce

The account is a store's address (`storeUrl`) and a REST API key (`consumerKey`, `consumerSecret`)
with Read/Write access; creating a webhook needs write. `CheckConnection` returns the normalized
host and path of the address as `account_id`, so a store in a subdirectory is its own account. It
cannot tell a read-only key: `SetTopicSubscription` answers that one with `PERMISSION_DENIED`. The
store needs WooCommerce 7.6 or newer and HTTPS on the standard port: an older one does not move an
order's time of change on a partial refund, so reconciliation would miss it. The key is sent in the
`Authorization` header only, never in the address.

A member types the address, so the adapter takes `catalog.Options.AccountHTTPClient`, by default a
client that refuses private addresses. It follows no redirect, reads at most 16 MiB of an answer and
reports an answer that is not JSON as temporarily unavailable.

The `customers` stream reads the registered customers; WooCommerce cannot list those changed in a
period, and guests appear in orders only.

The `orders` stream and the webhooks report each order that was paid, one with a payment date, as it
stands now, its refunds and cancellation included. An order in the trash is left out, as the store's
list does not show it, and so is a `failed` one, which can be paid again. The total is the order's own,
with tax and shipping after discounts, which a refund does not change and an edit of the order does. A
refund is one of the order's refunds that returns money. The import reads when each was made, one more
request for an order with refunds; a webhook does not carry it and gives the order's `updated_at`, as
both do for a cancellation, whose time WooCommerce does not keep. A line's unit price is its price
before discounts, with tax when the store's prices include it; a line sold by weight keeps its
fractional quantity, and one without a positive quantity or a readable price is left out. A paid order
with a currency, total, time or refund the contract cannot hold is `skipped` in the import and ignored
in a webhook. Lines carry the product and variation ids and no SKU: the API reads it from the product as
it is now, so changing it would restate a past order.

Cash on delivery is paid when the order is completed, and stays paid when it is refunded or cancelled
afterwards; bank transfer and cheque are paid when the store moves the order on from on hold. A third-party offline gateway cannot be recognized: if it moves
an unpaid order to processing, WooCommerce dates it paid and it is reported.

`CheckConnection` also reads the site's own addresses from the REST API index, without the key, and
answers `SETUP_REQUIRED` when the typed address is neither of them, such as one without the site's
`www`.

The `orders` topic creates the `order.created` and `order.updated` webhooks, signed with the
`webhookSecret` of the reception settings, as WooCommerce has no topic for a paid order. The second
also delivers refunds and cancellations. A delivery's id is a digest of the order it carries. No consent
is reported.

Logo: [source](https://woocommerce.com/wp-content/uploads/2024/12/cropped-logo-w-favicon.png?w=192)
