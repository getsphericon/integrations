# RetailCRM (Simla.com)

The account is the host of a system (`account`, such as `example.retailcrm.ru`, `example.retailcrm.pro`
or `example.simla.com`; the domains are those of the service's
[list](https://infra-data.retailcrm.tech/crm-domains.json)) and an API key (`apiKey`) with read access to orders, customers and reference
books (`order_read`, `customer_read`, `reference_read`), sent in the `X-API-KEY` header.
`CheckConnection` returns as `account_id` the host of the account's technical domain, which the system
states at `/api/system-info` without a key, so that one account typed by two addresses is one. A host
outside the listed domains is refused. The adapter calls that method and API v5 only, writes nothing and
takes `catalog.Options.HTTPClient`. The service allows 10 requests a second from an address and answers
503 beyond that, which is reported as throttled.

There are no live events: RetailCRM's webhooks are triggers that a person builds by hand. The `customers`
and `orders` streams read changes instead. A read of a period takes the history of changes in it, its
first page by the period's dates and the next ones by history id until the period's end, and then reads
the records it names as they stand now. A record removed since is left out, and its removal is not
reported. A full read pages the list by number, 100 customers or 50 orders; when the list has grown
shorter during the read, it steps back by as many pages as were removed. It can still miss a record when
the list changes and keeps the same total. The system writes its times without a zone, so each page reads
the account's time zone first.

Customers are those of the `customers` method: corporate customers are left out, their contact persons
are not. A customer is reported `UNSUBSCRIBED` when the system dates an unsubscribe from email
(`emailMarketingUnsubscribedAt`). The API marks that field deprecated, so an unsubscribe recorded only in
`customerSubscriptions` can be missed. Nobody is reported subscribed: a subscription category can
subscribe new customers by itself.

A customer's phone number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7
or 8 are read as a number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan,
Belarus, Georgia, Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that
country. Any other is passed as typed, as is one with an extension or other text beside it, or one that cannot
exist. Of several numbers the first that can be read is taken, or else the first.

The `orders` stream reports each order with a date of full payment (`fullPaidAt`), as it stands now,
timed by it. A partly paid order is left out. The total is `totalSumm`, and the currency the order's or
else its store's (`RUR` is written `RUB`). A line's price is the one before discounts, a cancelled line
is left out, and no SKU is given, as the API does not say that the article is the one at the time of
sale. An order whose status is in the system group `cancel` is reported cancelled. One that lost its date
of full payment on a refund is reported cancelled by a read of changes when it has a payment in the status
`returned`, and timed by that payment. A full read does not report it.

No refund is reported. A partial return of money is a payment of its own in the status `returned`, and the
API does not say whether `totalSumm` is already less by it, so reporting it could count it twice. Another
order that is no longer fully paid is no longer reported. When orders are merged, the one absorbed is
removed, and its history record names no total or payment to report it cancelled with: a paid order that
was absorbed stays counted beside the one it was merged into.

An order has no time of change of its own: `updated_at` is the latest of the times it names, leaving out
future ones and other payments' dates, and, in a read of changes, of its last history record.

Logo: [source](https://s3.eu-central-1.amazonaws.com/retailcrm-static/branding/retailcrm/favicon/apple-touch-icon.png),
the icon of RetailCRM's [API reference](https://rest-api-docs.retailcrm.ru/v5/).
