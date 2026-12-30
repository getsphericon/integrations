# InSales

The account is the technical host of a shop (`shop`, such as `example.myinsales.ru`) and an access key
made in the shop's admin under Extensions, For developers: its identifier (`apiId`) and password
(`apiPassword`), sent as Basic authentication. `CheckConnection` returns the host as `account_id`. A host
outside `myinsales.ru` is refused. The adapter takes `catalog.Options.HTTPClient`. A 404 means that no
shop answers at the host, which needs setup. InSales allows 500 requests of a shop in 5 minutes; beyond that a
call answers throttled.

The `customers` and `orders` streams read changes. They page as InSales documents it, by `updated_since`
and `from_id` in the order of the time of change and then the id, so a record changed during a read is
read again and none is passed over. InSales has no upper bound, so a read of a period stops at the first
record past it. A read also ends at a page shorter than asked that holds nothing new.

A customer's phone number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7
or 8 are read as a number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan,
Belarus, Georgia, Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that
country. Any other is passed as typed, as is one with an extension or other text beside it, or one that cannot
exist.

No subscription is reported. InSales marks a new client as subscribed unless told otherwise, so
`subscribe` is no consent, and `subscribe: false` does not tell an unsubscribe from a box left unticked.
A legal entity keeps no first or last name.

The `orders` stream and the webhooks report each order whose payment status is `paid`, as it stands now,
timed by `paid_at`, or by `created_at`, when it was placed, where `paid_at` is empty. The total is
`total_price`, the currency `currency_code` (`RUR` is written `RUB`), and a line's price the one before
the order's discounts. An order in the `declined` or `returned` status is reported cancelled at its time
of change, and one with a `paid_at` counts as paid whatever its payment status says now. InSales states
no refunded amount, so no refund is reported. An order in the `returning` status is not reported
cancelled. Any other order whose payment status goes back from `paid` is no longer reported.

The `orders` topic creates the `orders/create` and `orders/update` webhooks in JSON. InSales signs no
webhook, so their address carries a random token, the caller's secret of the address, passed as `webhookToken`
in `verification_settings`, and a callback gives only the order's id: `ResolveNotification` reads the order
from the shop. A delivery's id is a digest of the body. InSales does not promise to deliver every webhook, so
read the changes on a schedule too.

Logo: [source](https://cdn.insales-shop.ru/assets/1/6497/11884897/1798099919/apple-touch-icon.png), the
icon of [insales.ru](https://www.insales.ru/).
