# Intercom

The account is the access token of the workspace's own Intercom app (`accessToken`) and its `region`
(`us`, `eu` or `au`). The app needs to read users and companies, conversations and tickets.
`CheckConnection` returns the workspace's id as `account_id`.

The `contacts` stream reads the users and leads with an email address or a phone number through the
contact search, with the role as `custom.role`; one with neither is returned as `skipped`. One who unsubscribed from emails or marked one as spam
is unsubscribed; no one is subscribed. The search of a period is two days wider than the period on each
side, since Intercom documents its date filters both as exact and as cut to the day, and the answer is
cut to the period again, reaching ten minutes further back. Contacts are read newest first, and the read
ends at the first one older than that. Intercom gives no time of an unsubscription, so the caller dates
it as it imports it.

The Member subscribes the app to `conversation.user.created`, `conversation.admin.closed`,
`ticket.created` and `ticket.closed`, and saves the app's client secret as the `clientSecret` reception
setting. These report Conversation Opened, Conversation Closed, Ticket Opened and Ticket Closed, so a
conversation turned into a ticket is opened once as each. A conversation with several contacts and a ticket that is not a customer's are not reported.
Intercom sends no signed time beside the body, so a repeated delivery is told by the notification's id,
and no notification is refused for its age. A HEAD request, with
which Intercom checks an address, is answered without a signature.

Logo: [source](https://avatars.githubusercontent.com/u/6585?v=4&s=192)
