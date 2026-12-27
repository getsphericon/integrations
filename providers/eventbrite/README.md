# Eventbrite

Eventbrite is a Data source with the private token of the account. It is bound to one organization: an account that
belongs to several names it in `organizationId`.

- The `tickets` subscription creates one webhook in the organization with the actions `order.placed`, `order.refunded`,
  `order.updated`, `attendee.updated` and `attendee.checked_in`. Eventbrite signs nothing, so the address carries a
  random `token`, the caller's secret of the address, passed as `webhookToken` in `verification_settings`. Of
  a delivery only the ids in `api_url` are used: the callback returns a Notification reference, and
  `ResolveNotification` reads the order or the attendee with the account's token. `order.updated` is read as
  `order.placed`, so an order paid later is reported.
- The events are Ticket Purchased, Ticket Canceled and Event Attended, with `orderId`, `attendeeId`, `eventId`,
  `eventName`, `ticketClassName`, `startTime` and `endTime`. A free registration is a Ticket Purchased too.
- A ticket is its holder's by the address on it. A ticket without one, or marked "Info Requested", is the buyer's.
- A ticket is canceled when it is flagged `cancelled`, its status is Not Attending or Deleted, or its barcode is
  refunded. The `refunded` flag alone does not cancel it: a ticket refunded in part stays valid.
- An event is about one email address of an order: tickets of one address count once, and Ticket Canceled is reported
  only when the address holds none of the order's tickets. `attendeeId` names one of them.
- When a ticket's address is changed, the new holder gets a Ticket Purchased and the old one nothing, as Eventbrite
  does not say what the address was.
- One webhook carries at most 100 operations: an order of more than 50 addresses is reported without the names, and one
  of more than 100 addresses reports the first 100, by attendee id.
- The `attendees` stream imports people and reads changes. The `tickets` stream imports Ticket Purchased and Event
  Attended of the tickets still held, with the message ids of the live events. When Eventbrite refuses a continuation,
  the read starts again from the first page, once.
- No marketing consent is reported. Eventbrite can say that an address opted in
  (`contact_list_preferences.has_opted_in`), but a false does not tell a refusal from no answer, so it is not read.
  The answers to order questions are not read.

Logo: [source](https://github.com/eventbrite.png)
