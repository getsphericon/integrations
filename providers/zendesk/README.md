# Zendesk

The account is the `subdomain` of a Zendesk account and the identifier and secret of a confidential
OAuth client (`clientId`, `clientSecret`). Each operation takes a token of five minutes by the client
credentials grant, with the `users:read` scope to read and with `webhooks:read webhooks:write` to manage
the webhook. The token acts as the person who created the client, who must be an administrator. `CheckConnection` returns the subdomain as `account_id`, since
the API names no id of an account.

The `users` stream reads the end users with an email address or a phone number through the
incremental user export, without agents, deleted and suspended users. An end user with neither an email
address nor a phone number is returned as `skipped`. The export takes no end of a period, so a user
changed at or after it is left for the next read.

No address is `email_proven`: Zendesk's documentation contradicts itself on whether the `users:read` scope can read how an
address was verified.

Subscribing to the `tickets` topic creates the webhook of the `Ticket created` and
`Ticket status changed` events at the address and returns the secret Zendesk signs it with as
`signingSecret` in `verification_settings`. Each repeat returns the secret again, activates a
deactivated webhook, creates a missing one and replaces one that does not send both events. A
subscription that ends removes the webhooks of its address alone. Once the secret is read it comes with
the answer even beside an issue, as when the replaced webhook cannot be deleted. A trial account has at
most ten webhooks, and one more answers `SETUP_REQUIRED`. `CheckConnection` marks the topic
unavailable when the client's allowed scopes leave the webhook ones out. The adapter reports Ticket Opened for a new ticket and Ticket Closed for one that becomes solved, or closed
without having been solved. `ResolveNotification` reads the requester, and ignores one who is not an
end user. Neither the subject nor any text of a ticket is kept.

A ticket merged into another is closed by Zendesk and tagged `closed_by_merge`; a closing that carries
the tag is not reported. Zendesk does not document whether the status event of a merge carries the tag
already.

Logo: [source](https://avatars.githubusercontent.com/u/11525?v=4&s=192)
