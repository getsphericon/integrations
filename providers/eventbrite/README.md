# Eventbrite

Eventbrite is a Data source with the private token of the account. It is bound to one organization: an account that
belongs to several names it in `organizationId`.

- The `tickets` subscription creates one webhook in the organization with the actions `order.placed`, `order.refunded`,
  `attendee.updated` and `attendee.checked_in`. Eventbrite signs nothing, so the address carries a random `token`, which
  the answer returns as `webhookToken`. Of a delivery only the ids in `api_url` are used: the callback returns a
  Notification reference, and `ResolveNotification` reads the order or the attendee with the account's token.
- The events are Ticket Purchased, Ticket Canceled and Event Attended, with `orderId`, `eventId`, `eventName`,
  `ticketClassName`, `startTime` and `endTime`. A free registration is a Ticket Purchased too.
- An event is about one email address of an order: a buyer who fills their own address in for every guest is one person,
  under the buyer's name, and Ticket Canceled is reported only when the address holds none of the order's tickets.
  An attendee without an address is left out.
- The `attendees` stream imports people and reads changes. The `tickets` stream imports Ticket Purchased and Event
  Attended of the tickets still held, with the message ids of the live events.
- A ticket records no marketing consent. The answers to order questions are not read.

Logo: [source](https://github.com/eventbrite.png)
