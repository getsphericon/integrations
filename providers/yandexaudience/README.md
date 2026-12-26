# Yandex Audience

`providers/yandexaudience` keeps segments of [Yandex Audience](https://audience.yandex.ru/) in step with
lists of people, for ads in Yandex Direct. The account is a Yandex login (`login`), named exactly as
Yandex names it.

The adapter takes `catalog.Options.HTTPClient`, sends requests to `oauth.yandex.ru`, `login.yandex.ru` and
`api-audience.yandex.ru` only, and follows no redirect. It reads the kind of a refusal and nothing of its text.

## The app at Yandex

`OAuth` authorizes the login with the caller's own app, registered at <https://oauth.yandex.ru/client/new>:

- The type is "For user authorization", since the other type takes no redirect address of its own.
- The rights are the two of Yandex Audience: to read the parameters of segments, and to create and change
  them.

The adapter names no rights in its request, which gives a token all of those the app was registered with.

Yandex signs no callback, so the manifest says `unsigned_callback`. The exchange of a code asks Yandex whose
token it brought (`login.yandex.ru/info`, which answers a token with any rights), and gives the tokens only
when the login is the one named.

A refresh token ends together with the access token
([Token refresh](https://yandex.ru/dev/id/doc/en/tokens/refresh-client)). The adapter therefore tells the
caller an earlier end of the access token: half its life, and 90 days at most, which is how often Yandex
advises to refresh. Yandex revokes only tokens issued for a device, so a revocation is `UNSUPPORTED`: the
owner ends the access in their Yandex ID.

## Segments

A list is a file of the `unified` type
([Data requirements](https://yandex.ru/dev/audience/ru/intro/data-requirements)) with the columns
`email_SHA256` and `phone_SHA256`. An address is hashed in lowercase with its domain in ASCII, and a number as
its digits with the country code. An address with letters outside ASCII before the `@` is left out.

- **A change sends the whole list** (`modify_data` with `replace`). The file is put together in memory, about
  130 MB for a million people with both an address and a number, and is sent with its length once the list
  has been read to the end.
- **A new segment takes 100 people.** A shorter list is not sent, and the answer is `TOO_SMALL` with no
  segment.
- **A segment whose list has grown shorter than 100** is replaced with `check_size=false`. If Yandex refuses
  that, or the list is empty, the adapter deletes the segment, because the people who left the list would
  stay in it otherwise.
- **A segment that a look-alike segment was built from cannot be deleted.** Such a deletion is
  `SETUP_REQUIRED`.
- A segment is made in two requests, an upload and its confirmation. The adapter deletes an upload that is not
  confirmed. If that fails too, or the answer to the upload is lost, the upload stays at Yandex with no name,
  and the owner can delete it there.
- A segment whose making was not answered is found by its name, among those the login made from a file.
- The state of a segment is read from the list of all segments, since Yandex answers for no single
  one.

Yandex takes files of up to 1 GB, which is more than seven million people, and up to 24 hours to process one. It allows 10 changes of segments a minute, 100 an hour and 500 a
day for one login, refused ones included, and 5000 requests a day
([Quotas](https://yandex.ru/dev/audience/en/intro/quotas)). Beyond them the answer is `THROTTLED`.

## Not checked against a live account

These were taken from the documentation:

- That an app for user authorization can be given the rights of Yandex Audience.
- Whether `check_size=false` lets a replacement hold fewer than 100 people.
- What Yandex answers to a change of a segment it is still processing. Any refusal but those above is
  `TEMPORARILY_UNAVAILABLE`.
- Whether Yandex deletes an upload that nobody confirms.
- Whether a list whose processing failed is `no_changes` when it is sent again. The segment would then stay
  `FAILED` until the list changes.
- The status and the kind of a refused deletion. 400 and 409 are read as "in use".

## Left out

- Look-alike segments, segments of places and of site visitors.
- Accounts that made the login their representative.

Logo: [source](https://yastatic.net/s3/doc-binary/docs/support/audience/yandex-audiences_service-icon4.svg)
