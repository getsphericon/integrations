# Usedesk

The account is the secret key of an API channel (`apiToken`), sent as `api_token` in the form of every request to
`https://api.usedesk.ru`. A self-hosted Usedesk, which has an address of its own, is left out. Usedesk answers a
refusal with the status 200 and a [code](https://api.usedocs.ru/article/49506) in the body, which the adapter reads.
No method tells whose the key is, so `CheckConnection` returns the `company_id` of the first client as `account_id`,
or that of the first group in an account without clients. An account with neither answers `SETUP_REQUIRED`.

The `clients` stream reads the [clients](https://api.usedocs.ru/article/49507), 100 to a request; one with neither an
email address nor a phone number is returned as `skipped`. The list is filtered by the time of creation alone, so no
changes of a period are read, and its order is not documented: a client deleted during the read can hide another until
the next import. Usedesk keeps a name in one field, which is split at its first space, and a phone number as digits
alone. A number is given in E.164 when it has a plus. Without one, eleven digits that begin with 7 or 8 are read as a
number of Russia or Kazakhstan, and digits that begin with the code of Armenia, Azerbaijan, Belarus, Georgia,
Kyrgyzstan, Moldova, Tajikistan, Turkmenistan, Ukraine or Uzbekistan as a number of that country. Any other is passed
as typed, since the digits do not tell the country, as is one with an extension or other text beside it, or one that
cannot exist. Of several numbers the first that can be read is taken, or else the first. No one is subscribed or
unsubscribed: the API records neither.

The Member enters the address as the channel's Redirect URL by hand, turns on `JSON запрос` and the events of a new
and of a changed ticket, and saves the channel's `ID приложения` as the `applicationId` reception setting. Usedesk
[checks the address](https://api.usedocs.ru/article/49519) with a `ping` that carries no id, which is answered
without one. The documentation calls the `secret` of a delivery the application id, and [another
integration](https://github.com/SamohiddinCode/telegram-usedesk-bridge) reports accounts that send the secret key in
its place, so the Member may enter either; it can be a short number. Usedesk signs nothing: a
[delivery](https://api.usedocs.ru/article/49521) is checked by the id in its body, only the ids of the ticket and of
the change are taken from it, and `ResolveNotification` reads the ticket and its client. A body that is not JSON is
`MALFORMED`. A ticket made through the API is sent both as JSON and as a form, so its second delivery is refused.

The adapter reports Ticket Opened for a new ticket and Ticket Closed for one that becomes solved (2), or closed (3)
without having been solved, at the time the ticket's history gives. They are about the ticket's client, by email
address, or by phone number when there is none. A ticket whose first message is not the client's, a mailing, spam, a
deleted or merged ticket, also one closed afterwards, and a client marked as spam are ignored. An event also gives
the `city` and the `country` of the first address of the client that names either. Usedesk keeps a country as text,
so it is read from its code or its name in Russian or English, and one that is not known is left out. The import
gives neither: the list does not have them, and reading each client would take a request of its own. Neither the
subject nor any text of a ticket is kept. Usedesk does not document whether it repeats a failed delivery, and no
stream recovers one.

The adapter follows Usedesk's documentation and has not been run against a live account. Two things to check there:
that the id of a change in a delivery is its id in the history of the [ticket](https://api.usedocs.ru/article/33732),
without which no closing is reported, and whether the messages and the history stand in `ticket` or beside it. The
sample lacks a bracket, so both are read, and a closed ticket without a history is an error.

Logo: [source](https://avatars.githubusercontent.com/u/13417033?v=4&s=128)
