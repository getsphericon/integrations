# Recurly

The account is a private API key (`apiKey`) and the `region` of the site, `us` or `eu`. `CheckConnection`
returns the site's ID as `account_id`, and a key that lists no site or several is `SETUP_REQUIRED`; a sandbox is a site of its own. The `customers` stream reads every
account, or those changed in a period. Recurly records no marketing consent.

The customer's own webhook endpoint sends JSON webhooks, verified with its secret key (`signingSecret` of
the reception settings) from the `recurly-signature` header. XML webhooks are not signed and are refused.
The events reported are Subscription Started, Subscription Changed, Subscription Cancellation Scheduled,
Subscription Canceled (when it expires), Trial End Approached, Invoice Paid and Payment Failed. Invoice Paid
comes from `charge_invoice.paid`, and from `invoice.closed` for an invoice issued before the site had credit
invoices. A webhook
names no more than an object (its `id` is the object's, so a delivery is identified by the event, the object
and the event's time), so `ResolveNotification` reads it, and the properties are as of that read
(`properties_as_of`). A subscription that is to start later is not reported when it does, and neither are
pauses. A reactivation is Subscription Changed. Recurly's subscription says no billing interval, so
`interval` is left out.

Logo: [source](https://avatars.githubusercontent.com/u/144605?s=128&v=4)
