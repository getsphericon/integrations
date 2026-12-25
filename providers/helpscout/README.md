# Help Scout

The account is the App ID and App Secret of the Member's own app (`appId`, `appSecret`), created under Your
Profile, My apps. Each operation takes a token by the client credentials grant. It acts as the user who owns the app,
who needs the permission to access the contacts and companies directory and to manage webhooks. `CheckConnection`
returns the company's id as `account_id`, and marks the topic unavailable when the webhooks cannot be listed.

The `customers` stream reads the customers with an email address or a phone number through List Customers (v3); one
with neither is returned as `skipped`. A period is read by `modifiedSince`. It takes no end of a period, so a customer
changed at or after it is left for the next read. No one is subscribed or unsubscribed: the API records neither.

Subscribing to the `conversations` topic creates a webhook of the `convo.created` and `convo.status` events for all
inboxes and returns its secret as `signingSecret` in `verification_settings`. The adapter makes the secret, keeps the
one it returned before and writes the webhook with it on every repeat, replacing a deactivated one. The secret comes
beside an issue too when the webhook may have been written. A subscription that ends removes the webhooks of its address
alone. The adapter reports Conversation Opened for a new conversation and Conversation Closed for one that is closed,
about its primary customer, by email address, or by phone number when there is none. A conversation that a customer did
not start, spam, a deleted or draft one and one whose customer has neither are ignored; merges are not subscribed to.
Neither the subject nor any text of a conversation is kept. Help Scout sends no signed time or delivery id, so a repeated delivery is told by the
conversation and, for a closing, its time, and no callback is refused for its age.

Logo: [source](https://avatars.githubusercontent.com/u/2071395?s=128&v=4)
