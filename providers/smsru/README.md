# SMS.ru SMS

Settings version 1 uses the account's `api_id` (`apiId`). A sender is a name approved in the account
(`from`). Every request is a `POST` with the key in its body.

A send goes to one number. SMS.ru answers per number, so a refusal of the number is a definite
refusal even though the request succeeded. Only code 215 (SMS.ru's own list, after a spam complaint)
is reported as opted out: the account's stop list (209) takes any reason, so it refuses the number
and records no opt-out. A limit of one number (230, 232) and a sender not connected at the number's
operator (204) also refuse that number alone, and the account's daily limit (206) is a quota. A server error (500), a transport error, a
timeout or an unreadable answer leaves the send unconfirmed. The adapter never sets the `test`
parameter. A sender name is at most 11 characters and a message at most 8 parts.

## Delivery reports

Add the `https` callback URL of the sender in the account, under API Callback. A send takes no
callback URL of its own, and the list is the account's: every address on it gets the reports of every
message of the account. The adapter does not register or remove the address itself, because SMS.ru
keeps a list and a caller cannot be told which entry of it is its own.

SMS.ru does not sign callbacks. The adapter takes only message ids from one and reads each status
with the account's key (`sms/status`), so a forged callback cannot report anything false. It
acknowledges a callback with `100`, as SMS.ru requires, only when every message the callback calls
finished is final at the account or unknown to it; otherwise it returns what is final without the
acknowledgement. It returns an error when it cannot read the statuses. Delivered (103) and the failures 104 to 108 and 150 are reported; progress statuses are
not. A report names no phone number.

## What it leaves out

SMS.ru documents no inbound messages and no STOP keyword, so there are no replies. An opt-out shows
only as a refused send. The service does not report consent, and the adapter does not edit its stop
list. `CheckConnection` returns the balance and no `account_id`, and does not check the sender name.

[SMS.ru API](https://sms.ru/api)

Logo: [source](https://sms.ru/i/logo-blue-big.png), scaled down.
