# CloudPayments

Connect CloudPayments only when no connected store already reports the same orders, or revenue is
counted twice.

The account is a site: its Public ID (`publicId`) and API Secret (`apiSecret`), sent as HTTP Basic
authentication. `CheckConnection` asks `/test` and returns the Public ID as `account_id`.

Turning on the `payments` topic points the site's Pay, Fail, Confirm, Refund and Recurrent notifications
at the address. A site holds one address for each, so while any of the five is turned on and sends to
another address, the answer is `SETUP_REQUIRED` and nothing is changed. If the shop or another system uses
any of these notifications, leave them as they are and do not turn on events: payments can still be
imported. An address this source used before counts as another one. Turning the topic off turns off only
the notifications that still point at the address. The Check and Cancel notifications are not set; do not
enter the address for Check yourself. To set the addresses by hand, enter the one address for all five,
each with method POST, encoding UTF-8 and format CloudPayments, and the API Secret as `apiSecret` of the
reception settings.

Notifications are verified by `Content-HMAC`, over the body as sent, and answered with `{"code":0}`. None
names its kind, so it is told by its fields.

- A payment that is `Completed` (Pay) is an order with its total and currency. A two-stage payment is one
  once confirmed (Confirm): it is read (`/payments/get`) for the time and the amount of the confirmation.
  CloudPayments sends no items, so an order has no lines. An authorization is not money received and is
  not reported.
- A refund is read, and its payment with it (`/payments/get`), and reported as that order with the refund
  once it is completed. A declined one is not reported. When the read finds no refund, the notification's
  amount and time are recorded if it says `Completed`, or names a `PaymentMethod` other than `Sbp`, or
  names none and the payment was made by card. Otherwise the refund is read again later, since one made
  by SBP can still be declined.
- A declined payment is Payment Failed.
- A subscription is Subscription Started when it is `Active` before its second payment, and Subscription
  Canceled when it is `Cancelled`, `Rejected` or `Expired`, which is its `cancellationReason`. `PastDue`
  is not reported. Recurrent notifications carry no time, so the time they arrived is used.

Chargebacks are not reported. Invoice Paid is not sent, and the order of a renewal names no subscription.

The `payments` stream imports the orders and refunds of the payments created before events were turned on,
from `/v2/payments/list`. It lists by the time of creation only, so changes are not read; import again to
get them.

People are matched by email alone: a payment, a failure or a subscription without one is left out.
`AccountId` is the shop's own ID of a payer and is not used. Test payments (`TestMode`) and card payouts are
never reported. Recurrent notifications carry no sign of test mode, so the subscriptions of a site in test
mode are reported as real ones. CloudPayments records no marketing consent.

Logo: [source](https://github.com/cloudpayments.png?size=128)
