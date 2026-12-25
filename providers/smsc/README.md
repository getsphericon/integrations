# SMSC SMS

For [SMSC](https://smsc.ru). Settings version 1 uses an API key (`apiKey`) and, for delivery reports
and replies, a secret of your own (`callbackSecret`). A sender is a name registered in the account
(`from`). Every request is a `POST` with the key in its body.

A send goes to one number, with a random message id of its own: SMSC's ids are not unique, and its
reports name a message by this id and the number. A message is at most 1000 characters. SMSC reads
commands in a text, so the adapter refuses one with a line of `~~~` (what follows it is not sent) or
one that starts with a prefix such as `__CALL__`, `__VIBER__`, `__MAIL__` or `__PING__`. A transport
error, a timeout or an unreadable answer leaves the send unconfirmed. SMSC refuses the same request
repeated within a minute.

## Delivery reports and replies

In the user settings of the account, set the handler address to the callback URL of the sender
followed by `?charset=utf-8&sha1=<callback secret>`; `md5` works too, and `fmt` must be left out. A
send takes no callback URL of its own. The account has one address, which gets the reports of every
message sent through the API, and no report of a message sent from the SMSC site. SMSC repeats a
callback that is answered with a code other than 200 or 404.

`VerifyCallback` checks the hash, which covers the id, number and status of a report, or the number,
text and receiving number of a reply. The other fields, such as the error code, are not covered, so no
error code marks a number as dead. A report carries its hash as `signed_nonce`, which the caller
holds to one body: a repeat with the same id, number and status but another body is refused. A reply
carries none, since two equal replies share a hash and the second would be lost.
Replies need a number rented from SMSC. Delivered and failed statuses are reported; a status that
SMSC never got from the operator (error 245) is not.

## Test mode

An account can be set to virtual sending, in which nothing reaches anyone and every message ends as
delivered. Keep it off. A report of such a message carries error 200 and is returned as undelivered;
neither a send nor the connection check can tell the mode.

## What it leaves out

SMSC handles no STOP keyword, so a reply is returned as it was written and is not marked as an
opt-out. Status 23 covers stop lists, duplicates, flood and filters, so it is a plain failure. The
adapter does not read or edit the SMSC stop list and reports no consent. `CheckConnection` returns the
balance and no `account_id`, and does not check the sender name.

Logo: [source](https://smsc.ru/apple-touch-icon.png)
