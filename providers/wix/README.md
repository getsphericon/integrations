# Wix

The account is an API key of the Wix account that owns the site (`apiKey`) with the Read Contacts and
Read Orders permissions, and the site's ID (`siteId`), which `CheckConnection` returns as `account_id`.
The adapter takes `catalog.Options.HTTPClient` and sends the key to `www.wixapis.com` only. A 400, 404 or
428 means a wrong site ID or a site that lacks what is read, which needs setup.

The `contacts` stream reads the site's contacts that have an email or a phone. A contact whose
subscription status Wix keeps as `SUBSCRIBED` or `UNSUBSCRIBED` is reported so, with the time of the
status; `NOT_SET` and `PENDING` are no answer. Addresses, labels, birth dates and extended fields are
not read.

The `orders` stream and the webhooks report each order money was received for, as it stands now: a
payment status of paid or (partly) refunded, whether the money was taken online, offline or at a point
of sale. An order paid only in part counts once money of it was returned or it was cancelled, with what
was paid as its total. A test order, a rejected one, one whose checkout was not completed and one that
cost nothing are left out, and an order without the buyer's email is skipped. An order's time is that
of its purchase, as Wix keeps none of payment on the order; a cancellation gives the order's time of
change; amounts are in the order's currency. Refunds are the succeeded transactions of the order's
refund records, read from Order Transactions, each once none of its transactions is under way. A
refunded order with less paid than its price, a deposit, has what was paid as its total. A refunded
order whose transactions Wix leaves out, as it does for one the key may not read, is skipped.
Chargebacks are not reported. A page holds ten orders.

Both streams read changes by `updatedDate`. It is not confirmed that a change of a contact's subscription
status moves it, as Wix materializes the status from another system, so a read of changes may miss an
opt-out; a full read of the contacts brings it.

Wix creates no webhooks by API, so they are optional and set by hand: the site's owner makes an app for
their own site, which needs no review, subscribes the Order Approved, Payment Status Updated, Order
Canceled and Order Transactions Refund Completed webhooks to the receiving address, installs the app on
the site, and puts the app's public key into the reception settings (`publicKey`). A delivery is a JWT
signed with RS256. One whose event is older than 72 hours is refused, past the two days Wix retries
for. A callback names the order only, and `ResolveNotification` reads it from the account's site, so an
order of another site the app is installed on is ignored.

Logo: [source](https://www.wix.com/favicon.ico)
